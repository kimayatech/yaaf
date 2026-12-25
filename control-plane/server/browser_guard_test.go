package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

func TestBrowserGuardWithoutAuth(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowedOrigins = []string{"http://127.0.0.1:8080", "https://yaaf.example.com"}
	e.srv.Governance.RegisterAPIKey("good-key", enterprise.Principal{Subject: "ci", Role: enterprise.RoleAdmin})
	_, minted := e.do(http.MethodPost, "/v1/auth/end-user-token", "", map[string]any{"endUserId": "u1"})
	jwt, _ := minted["token"].(string)
	if jwt == "" {
		t.Fatalf("no end-user token: %v", minted)
	}

	const local = "127.0.0.1:8080"
	cases := []struct {
		name, host string
		hdr        map[string]string
		path       string
		want       bool // allowed
	}{
		{"curl", local, nil, "", true},
		{"studio", local, map[string]string{"Origin": "http://127.0.0.1:8080"}, "", true},
		{"local dev server", local, map[string]string{"Origin": "http://localhost:5174", "Sec-Fetch-Site": "cross-site"}, "", true},
		{"ipv6 loopback", "[::1]:8080", map[string]string{"Origin": "http://[::1]:8080"}, "", true},
		{"lan address", "192.168.1.5:8080", map[string]string{"Origin": "http://192.168.1.5:8080"}, "", true},
		{"compose service", "yaaf:8080", nil, "", true},
		{"docker desktop", "host.docker.internal:8080", nil, "", true},
		{"kubernetes service", "yaaf.yaaf-system.svc.cluster.local:8080", nil, "", true},
		{"allowed origin", local, map[string]string{"Origin": "https://yaaf.example.com"}, "", true},
		{"allowed host", "yaaf.example.com", nil, "", true},
		{"cross-site navigation", local, map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"}, "", true},
		{"valid key from another site", local, map[string]string{"Origin": "https://app.test", "X-Yaaf-API-Key": "good-key"}, "", true},
		{"end-user token from another site", local, map[string]string{"Origin": "https://app.test", "Authorization": "Bearer " + jwt}, "", true},
		{"end-user token in the stream URL", local, map[string]string{"Origin": "https://app.test"}, "?access_token=" + jwt, true},

		{"another site", local, map[string]string{"Origin": "https://evil.test"}, "", false},
		{"another site by address", local, map[string]string{"Origin": "http://203.0.113.9"}, "", false},
		{"lookalike origin", local, map[string]string{"Origin": "http://localhost.evil.test"}, "", false},
		{"allowed host, wrong scheme", local, map[string]string{"Origin": "http://yaaf.example.com"}, "", false},
		{"sandboxed page", local, map[string]string{"Origin": "null"}, "", false},
		{"cross-site image", local, map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors"}, "", false},
		{"made-up key", local, map[string]string{"Origin": "https://evil.test", "X-Yaaf-API-Key": "nope"}, "", false},
		{"made-up token", local, map[string]string{"Origin": "https://evil.test", "Authorization": "Bearer a.b.c"}, "", false},
		{"dns rebinding", "evil.test:8080", map[string]string{"Origin": "http://evil.test:8080"}, "", false},
		{"dns rebinding read", "evil.test:8080", nil, "", false},
		{"rebinding lookalike", "127.0.0.1.evil.test:8080", nil, "", false},
	}
	h := e.srv.Handler()
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for _, c := range cases {
			t.Run(method+" "+c.name, func(t *testing.T) {
				r := httptest.NewRequest(method, "/v1/agents"+c.path, nil)
				r.Host = c.host
				for k, v := range c.hdr {
					r.Header.Set(k, v)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if got := w.Code != http.StatusForbidden; got != c.want {
					t.Errorf("status %d (%s), want allowed=%v", w.Code, w.Body, c.want)
				}
			})
		}
	}
}

func TestBrowserGuardOffWhenAuthIsEnforced(t *testing.T) {
	e := newTestEnv(t)
	e.srv.Governance.SetEnforceAuth(true)
	r := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	r.Host = "yaaf.acme.test"
	r.Header.Set("Origin", "https://evil.test")
	w := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401 from the normal credential check", w.Code)
	}
}

func TestBrowserGuardExemptsHealthEndpoints(t *testing.T) {
	e := newTestEnv(t)
	h := e.srv.Handler()
	for _, path := range []string{"/healthz", "/v1/healthz"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Host = "evil.test:8080"
		r.Header.Set("Origin", "https://evil.test")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Errorf("GET %s status %d, want 200", path, w.Code)
		}
	}
}

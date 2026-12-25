package llmproxy

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAllowedLLMPath(t *testing.T) {
	ok := []string{"v1/messages", "v1/messages/count_tokens", "v1/chat/completions", "chat/completions", "v1/responses", "v1beta/models/gemini-3.8-flash:streamGenerateContent"}
	bad := []string{"v1/organizations/keys", "v1/files", "v1/fine_tuning/jobs", "v1/../admin/messages", "v1/models/x:deleteModel", "v1/%2e%2e/messages", "v1/threads/t1/messages", "v1/models"}
	for _, p := range ok {
		if !allowedLLMPath("POST", p) {
			t.Errorf("POST %q refused", p)
		}
	}
	for _, p := range bad {
		if allowedLLMPath("POST", p) {
			t.Errorf("POST %q allowed", p)
		}
	}
	if !allowedLLMPath("GET", "v1/models") || allowedLLMPath("DELETE", "v1/messages") || allowedLLMPath("GET", "v1/messages") {
		t.Error("method checks are wrong")
	}
}

func TestProxyInjectsKeyAndStripsSessionToken(t *testing.T) {
	var gotPath, gotQuery, gotKey string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotKey = r.URL.Path, r.URL.RawQuery, r.Header.Get("x-goog-api-key")
		io.WriteString(w, "ok")
	}))
	defer up.Close()

	p := New()
	if _, err := p.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer p.Close(t.Context())
	p.RegisterSession(&Session{Token: "yaaf_sess_x", Providers: map[string]ProviderTarget{
		"google": {BaseURL: up.URL, APIKey: "real-key"},
	}})

	resp, err := http.Post(p.ProviderURL("google")+"/v1beta/models/m:generateContent?key=yaaf_sess_x&alt=sse", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if gotPath != "/v1beta/models/m:generateContent" || strings.Contains(gotQuery, "yaaf_sess_x") || gotQuery != "alt=sse" || gotKey != "real-key" {
		t.Fatalf("upstream saw path=%q query=%q key=%q", gotPath, gotQuery, gotKey)
	}

	// A provider the session was not given is refused.
	req, _ := http.NewRequest("POST", p.ProviderURL("anthropic")+"/v1/messages", strings.NewReader("{}"))
	req.Header.Set("x-api-key", "yaaf_sess_x")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("unconfigured provider status %d, want 502", resp.StatusCode)
	}
}

func TestGeminiKeyIsNotSentAsBearerToken(t *testing.T) {
	var got http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header }))
	defer up.Close()
	p := New()
	if _, err := p.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer p.Close(t.Context())
	target := ProviderTarget{BaseURL: up.URL, APIKey: "real-key"}
	p.RegisterSession(&Session{Token: "yaaf_sess_x", Providers: map[string]ProviderTarget{"gemini": target, "google": target}})

	for provider, call := range map[string]struct{ path, auth string }{
		"gemini": {"/v1beta/models/m:streamGenerateContent", ""}, // Google answers 401 to a key sent as a bearer token
		"google": {"/chat/completions", "Bearer real-key"},
	} {
		req, _ := http.NewRequest("POST", p.ProviderURL(provider)+call.path, strings.NewReader("{}"))
		req.Header.Set("x-goog-api-key", "yaaf_sess_x")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got.Get("x-goog-api-key") != "real-key" || got.Get("Authorization") != call.auth {
			t.Errorf("%s: upstream saw x-goog-api-key %q and Authorization %q, want the key and %q", provider, got.Get("x-goog-api-key"), got.Get("Authorization"), call.auth)
		}
	}
}

func TestWildcardBindAdvertisesLoopback(t *testing.T) {
	p := New()
	if _, err := p.Start("0.0.0.0:0"); err != nil {
		t.Fatal(err)
	}
	defer p.Close(t.Context())
	if !strings.HasPrefix(p.BaseURL(), "http://127.0.0.1:") {
		t.Fatalf("BaseURL = %s", p.BaseURL())
	}
}

func TestProxyDoesNotFollowRedirects(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			leaked = true
		}
		io.WriteString(w, "followed")
	}))
	defer other.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/organizations/keys", http.StatusTemporaryRedirect)
	}))
	defer up.Close()

	p := New()
	if _, err := p.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer p.Close(t.Context())
	p.RegisterSession(&Session{Token: "yaaf_sess_r", Providers: map[string]ProviderTarget{
		"anthropic": {BaseURL: up.URL, APIKey: "real-key"},
	}})
	req, _ := http.NewRequest("POST", p.ProviderURL("anthropic")+"/v1/messages", strings.NewReader("{}"))
	req.Header.Set("x-api-key", "yaaf_sess_r")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("status %d, want the upstream's 307 passed through", resp.StatusCode)
	}
	if leaked {
		t.Fatal("proxy followed the redirect and sent the provider key to its target")
	}
}

func TestBlockPrivateNetworksRefusesLoopbackUpstream(t *testing.T) {
	hit := false
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		io.WriteString(w, "ok")
	}))
	defer up.Close()

	p := New()
	if _, err := p.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer p.Close(t.Context())
	p.RegisterSession(&Session{Token: "yaaf_sess_p", Providers: map[string]ProviderTarget{
		"openai": {BaseURL: up.URL + "/v1", BlockPrivateNetworks: true},
		"pi":     {BaseURL: up.URL + "/v1"}, // operator-configured local endpoint
	}})
	post := func(provider string) int {
		req, _ := http.NewRequest("POST", p.ProviderURL(provider)+"/v1/chat/completions", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer yaaf_sess_p")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("openai"); code != http.StatusBadGateway || hit {
		t.Fatalf("agent-chosen loopback upstream: status %d hit=%v, want 502 and no request", code, hit)
	}
	if code := post("pi"); code != http.StatusOK || !hit {
		t.Fatalf("operator-configured loopback upstream: status %d hit=%v, want 200", code, hit)
	}
}

func TestIsPublicIP(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "0.0.0.0", "100.64.0.1", "255.255.255.255", "::1", "fe80::1", "fd00:ec2::254", "::ffff:127.0.0.1", "::"} {
		if IsPublicIP(net.ParseIP(s)) {
			t.Errorf("IsPublicIP(%s) = true", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "160.79.104.10", "2606:4700::1111"} {
		if !IsPublicIP(net.ParseIP(s)) {
			t.Errorf("IsPublicIP(%s) = false", s)
		}
	}
}

func TestJoinUpstreamURLKeepsBaseQuery(t *testing.T) {
	got, err := joinUpstreamURL("https://res.openai.azure.com/openai/deployments/d?api-version=2024-10-21", "chat/completions", url.Values{"alt": {"sse"}, "api-version": {"evil"}})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(got)
	if u.Path != "/openai/deployments/d/chat/completions" || u.Query().Get("api-version") != "2024-10-21" || u.Query().Get("alt") != "sse" {
		t.Fatalf("joined url = %s", got)
	}
}

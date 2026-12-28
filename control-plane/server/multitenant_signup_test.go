package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

func sessionCookieFrom(t *testing.T, resp *http.Response) string {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == enterprise.SessionCookieName && c.Value != "" {
			return c.Name + "=" + c.Value
		}
	}
	t.Fatalf("expected session cookie, got location=%q", resp.Header.Get("Location"))
	return ""
}

func TestOpenSSOSignupAndWebhookNotification(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateWebhooks = true
	idp := newFakeIdP(t, "studio")

	g := e.srv.Governance
	g.SetEnforceAuth(true)
	g.RegisterAPIKey("root", enterprise.Principal{Subject: "root@operator.io", Role: enterprise.RoleAdmin})

	// Capture signed webhook deliveries for member.signed_up.
	var mu sync.Mutex
	var events []map[string]any
	var eventHeaders []string
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		events = append(events, body)
		eventHeaders = append(eventHeaders, r.Header.Get("X-Yaaf-Event"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer sink.Close()

	// Operator enables OIDC SSO with open self-serve signup and allowedDomains for operators.
	resp, ssoOut := e.do(http.MethodPut, "/v1/auth/sso", "root", map[string]any{
		"enabled":        true,
		"protocol":       "oidc",
		"displayName":    "Google",
		"issuer":         idp.ts.URL,
		"clientId":       "studio",
		"clientSecret":   "secret",
		"enforceSso":     true,
		"openSignup":     true,
		"allowedDomains": []string{"operator.io"},
		"defaultRole":    "developer",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /v1/auth/sso: %d %v", resp.StatusCode, ssoOut)
	}
	if ssoOut["openSignup"] != true {
		t.Fatalf("expected openSignup=true in SSO response, got %v", ssoOut)
	}

	// Public GET /v1/auth/sso exposes openSignup so SignIn page renders signup copy.
	resp, pub := e.do(http.MethodGet, "/v1/auth/sso", "", nil)
	if resp.StatusCode != http.StatusOK || pub["openSignup"] != true {
		t.Fatalf("public GET /v1/auth/sso: %d %v", resp.StatusCode, pub)
	}

	// Operator subscribes a webhook to member.signed_up.
	resp, whOut := e.do(http.MethodPost, "/v1/webhooks", "root", map[string]any{
		"url":    sink.URL,
		"events": []string{"member.signed_up"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("operator create member.signed_up webhook: %d %v", resp.StatusCode, whOut)
	}

	// 1. Self-serve signup: external user alice@gmail.com signs in via OIDC.
	idp.email = "alice@gmail.com"
	idp.sub = "sub-alice"
	loginResp := idp.login(e, "/")
	aliceCookie := sessionCookieFrom(t, loginResp)

	// Verify /v1/me for Alice: non-operator admin of her own newly created org + workspace.
	resp, me := e.do(http.MethodGet, "/v1/me", "", nil, "Cookie", aliceCookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice /v1/me: %d %v", resp.StatusCode, me)
	}
	if me["isOperator"] != false {
		t.Fatalf("alice should not be operator: %v", me)
	}
	ws := me["workspace"].(map[string]any)
	wsID := ws["id"].(string)
	orgID := me["orgId"].(string)
	if wsID == "" || wsID == "default" || !strings.HasPrefix(wsID, "ws_") {
		t.Fatalf("expected isolated ws_* workspace for alice, got %q", wsID)
	}
	if orgID == "" || orgID == enterprise.DefaultOrgID || !strings.HasPrefix(orgID, "org_") {
		t.Fatalf("expected isolated org_* organization for alice, got %q", orgID)
	}
	principal := me["principal"].(map[string]any)
	if principal["role"] != "admin" || principal["tenantId"] != wsID {
		t.Fatalf("expected alice to be admin of %s, got %v", wsID, principal)
	}

	// Wait for async member.signed_up webhook delivery.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if len(events) != 1 || eventHeaders[0] != "member.signed_up" {
		mu.Unlock()
		t.Fatalf("expected 1 member.signed_up webhook, got %d (%v)", len(events), eventHeaders)
	}
	evData := events[0]["data"].(map[string]any)
	mu.Unlock()
	if evData["email"] != "alice@gmail.com" || evData["workspaceId"] != wsID || evData["orgId"] != orgID || evData["source"] != "signup" {
		t.Fatalf("unexpected signup webhook payload: %v", evData)
	}

	// 2. Returning login for Alice does NOT create another workspace or emit another signup webhook.
	idp.login(e, "/")
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	if len(events) != 1 {
		mu.Unlock()
		t.Fatalf("repeat login should not re-emit member.signed_up, got %d", len(events))
	}
	mu.Unlock()

	// 3. Operator-domain user bob@operator.io joins the operator workspace (isOperator=true)
	// and emits member.signed_up with source="sso", workspaceId="default".
	idp.email = "bob@operator.io"
	idp.sub = "sub-bob"
	bobCookie := sessionCookieFrom(t, idp.login(e, "/"))
	resp, bobMe := e.do(http.MethodGet, "/v1/me", "", nil, "Cookie", bobCookie)
	if resp.StatusCode != http.StatusOK || bobMe["isOperator"] != true || bobMe["workspace"].(map[string]any)["id"] != "default" {
		t.Fatalf("operator-domain user should join default workspace as operator: %v", bobMe)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if len(events) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 member.signed_up events after bob's first login, got %d", len(events))
	}
	bobEvData := events[1]["data"].(map[string]any)
	mu.Unlock()
	if bobEvData["email"] != "bob@operator.io" || bobEvData["workspaceId"] != "default" || bobEvData["source"] != "sso" {
		t.Fatalf("unexpected operator-domain signup webhook payload: %v", bobEvData)
	}
	// Repeat login for bob does not emit another signup event.
	idp.login(e, "/")
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	if len(events) != 2 {
		mu.Unlock()
		t.Fatalf("repeat login for bob should not re-emit member.signed_up, got %d", len(events))
	}
	mu.Unlock()

	// 4. Non-operator admin Alice cannot subscribe to member.signed_up webhook.
	resp, whList := e.do(http.MethodGet, "/v1/webhooks", "", nil, "Cookie", aliceCookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice GET /v1/webhooks: %d", resp.StatusCode)
	}
	if strings.Contains(toJSON(whList["events"]), "member.signed_up") {
		t.Fatalf("non-operator GET /v1/webhooks exposed member.signed_up: %v", whList)
	}
	resp, _ = e.do(http.MethodPost, "/v1/webhooks", "", map[string]any{
		"url":    sink.URL,
		"events": []string{"member.signed_up"},
	}, "Cookie", aliceCookie, "Origin", e.ts.URL)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-operator subscribing to member.signed_up: got %d, want 403", resp.StatusCode)
	}

	// 5. Turning OpenSignup off rejects new uninvited external sign-ins.
	resp, _ = e.do(http.MethodPut, "/v1/auth/sso", "root", map[string]any{
		"enabled":        true,
		"protocol":       "oidc",
		"issuer":         idp.ts.URL,
		"clientId":       "studio",
		"enforceSso":     true,
		"openSignup":     false,
		"allowedDomains": []string{"operator.io"},
		"defaultRole":    "developer",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable openSignup: %d", resp.StatusCode)
	}
	idp.email = "stranger@gmail.com"
	idp.sub = "sub-stranger"
	strangerResp := idp.login(e, "/")
	if !strings.HasPrefix(strangerResp.Header.Get("Location"), "/signin?error=") {
		t.Fatalf("expected stranger to be rejected when openSignup=false, got location=%q", strangerResp.Header.Get("Location"))
	}
}

func TestMultiTenantFullIsolationBetweenSignedUpOrgs(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-host-operator-only-secret")
	e := newTestEnv(t)
	idp := newFakeIdP(t, "studio")
	g := e.srv.Governance
	g.SetEnforceAuth(true)
	g.RegisterAPIKey("root", enterprise.Principal{Subject: "root@op.io", Role: enterprise.RoleAdmin})

	if _, err := g.UpdateSSO(enterprise.SSOConfig{
		Enabled: true, Protocol: "oidc", Issuer: idp.ts.URL, ClientID: "studio", ClientSecret: "s",
		EnforceSSO: true, OpenSignup: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Sign up Org A (Alice) and Org B (Bob) via OIDC.
	idp.email, idp.sub = "alice@alpha.test", "sub-a"
	aliceCookie := sessionCookieFrom(t, idp.login(e, "/"))
	idp.email, idp.sub = "bob@beta.test", "sub-b"
	bobCookie := sessionCookieFrom(t, idp.login(e, "/"))

	_, aliceMe := e.do(http.MethodGet, "/v1/me", "", nil, "Cookie", aliceCookie)
	_, bobMe := e.do(http.MethodGet, "/v1/me", "", nil, "Cookie", bobCookie)
	wsA := aliceMe["workspace"].(map[string]any)["id"].(string)
	orgA := aliceMe["orgId"].(string)
	wsB := bobMe["workspace"].(map[string]any)["id"].(string)
	orgB := bobMe["orgId"].(string)
	if wsA == wsB || orgA == orgB {
		t.Fatalf("orgs/workspaces collided: A=(%s,%s) B=(%s,%s)", orgA, wsA, orgB, wsB)
	}

	// Helper to make authenticated cookie requests with Origin header for writes.
	doAs := func(cookie, method, path string, body any, extra ...string) (*http.Response, map[string]any) {
		hdrs := append([]string{"Cookie", cookie, "Origin", e.ts.URL}, extra...)
		return e.do(method, path, "", body, hdrs...)
	}

	// --- 1. Model providers & host env isolation ---
	// Operator saves a Vault key on default for anthropic; host env has OPENAI_API_KEY.
	resp, _ := e.do(http.MethodPut, "/v1/model-providers/anthropic", "root", map[string]any{"apiKey": "sk-ant-operator-secret"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("operator save anthropic key: %d", resp.StatusCode)
	}
	// Org A must NOT inherit operator's host OPENAI_API_KEY or default's Anthropic Vault key.
	resp, provA := doAs(aliceCookie, http.MethodGet, "/v1/model-providers", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice GET /v1/model-providers: %d %v", resp.StatusCode, provA)
	}
	for _, raw := range provA["providers"].([]any) {
		pm := raw.(map[string]any)
		if pm["source"] != "unconfigured" {
			t.Errorf("fresh tenant Org A provider %v should be unconfigured, got source=%v", pm["provider"], pm["source"])
		}
	}
	if _, key, ok := e.srv.ResolveModelProvider(dataplane.WithTenant(context.Background(), wsA), "anthropic"); ok || key != "" {
		t.Fatalf("Org A resolved operator's anthropic key: ok=%v", ok)
	}
	// Org A configures its own OpenAI key; Org B still sees openai unconfigured.
	resp, _ = doAs(aliceCookie, http.MethodPut, "/v1/model-providers/openai", map[string]any{"apiKey": "sk-alpha-openai-key"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice save openai key: %d", resp.StatusCode)
	}
	if _, key, ok := e.srv.ResolveModelProvider(dataplane.WithTenant(context.Background(), wsA), "openai"); !ok || key != "sk-alpha-openai-key" {
		t.Fatalf("Org A resolve own openai key: ok=%v key=%q", ok, key)
	}
	if _, key, ok := e.srv.ResolveModelProvider(dataplane.WithTenant(context.Background(), wsB), "openai"); ok || key != "" {
		t.Fatalf("Org B resolved Org A's openai key: ok=%v", ok)
	}
	// GET /v1/models reflects per-tenant readiness.
	resp, modelsA := doAs(aliceCookie, http.MethodGet, "/v1/models", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice GET /v1/models: %d", resp.StatusCode)
	}
	resp, modelsB := doAs(bobCookie, http.MethodGet, "/v1/models", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob GET /v1/models: %d", resp.StatusCode)
	}
	readyFor := func(out map[string]any, harness string) bool {
		for _, h := range out["harnesses"].([]any) {
			hm := h.(map[string]any)
			if hm["harness"] == harness {
				r, _ := hm["ready"].(bool)
				return r
			}
		}
		return false
	}
	if !readyFor(modelsA, "openai-agents-sdk") || readyFor(modelsA, "claude-agent-sdk") {
		t.Fatalf("Org A readiness wrong: %v", modelsA)
	}
	if readyFor(modelsB, "openai-agents-sdk") || readyFor(modelsB, "claude-agent-sdk") {
		t.Fatalf("Org B should have no paid providers ready: %v", modelsB)
	}

	// --- 2. Workspace secrets isolation ---
	resp, _ = e.do(http.MethodPost, "/v1/secrets", "root", map[string]any{"name": "SHARED_KEY", "value": "op-val"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("root store secret: %d", resp.StatusCode)
	}
	resp, _ = doAs(aliceCookie, http.MethodPost, "/v1/secrets", map[string]any{"name": "CRM_KEY", "value": "alpha-crm"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice store secret: %d", resp.StatusCode)
	}
	resp, _ = doAs(bobCookie, http.MethodPost, "/v1/secrets", map[string]any{"name": "CRM_KEY", "value": "beta-crm"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("bob store secret: %d", resp.StatusCode)
	}
	_, secA := doAs(aliceCookie, http.MethodGet, "/v1/secrets", nil)
	if strings.Contains(toJSON(secA), "SHARED_KEY") || !strings.Contains(toJSON(secA), "CRM_KEY") {
		t.Fatalf("Org A secrets wrong: %v", secA)
	}
	if val, ok, _ := e.srv.Vault.GetWorkspaceSecretForTenant(context.Background(), wsA, "CRM_KEY"); !ok || val != "alpha-crm" {
		t.Fatalf("Org A secret lookup: ok=%v val=%q", ok, val)
	}
	if val, ok, _ := e.srv.Vault.GetWorkspaceSecretForTenant(context.Background(), wsB, "CRM_KEY"); !ok || val != "beta-crm" {
		t.Fatalf("Org B secret lookup: ok=%v val=%q", ok, val)
	}
	// Deleting Org A's CRM_KEY does not touch Org B's CRM_KEY.
	resp, _ = doAs(aliceCookie, http.MethodDelete, "/v1/secrets/CRM_KEY", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice delete secret: %d", resp.StatusCode)
	}
	if val, ok, _ := e.srv.Vault.GetWorkspaceSecretForTenant(context.Background(), wsB, "CRM_KEY"); !ok || val != "beta-crm" {
		t.Fatalf("deleting Org A secret affected Org B: ok=%v val=%q", ok, val)
	}

	// --- 3. MCP servers & tool governance isolation ---
	resp, mcpA := doAs(aliceCookie, http.MethodPost, "/v1/mcp-servers", map[string]any{
		"name": "billing", "url": "https://mcp.alpha.example/mcp", "auth": map[string]any{"type": "none"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice create MCP: %d %v", resp.StatusCode, mcpA)
	}
	mcpAID := mcpA["id"].(string)
	_, mcpListB := doAs(bobCookie, http.MethodGet, "/v1/mcp-servers", nil)
	if strings.Contains(toJSON(mcpListB), mcpAID) {
		t.Fatalf("Org B saw Org A's MCP server: %v", mcpListB)
	}
	if resp, _ := doAs(bobCookie, http.MethodGet, "/v1/mcp-servers/"+mcpAID, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("Org B GET Org A's MCP: %d, want 404", resp.StatusCode)
	}
	if resp, _ := doAs(bobCookie, http.MethodDelete, "/v1/mcp-servers/"+mcpAID, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("Org B DELETE Org A's MCP: %d, want 404", resp.StatusCode)
	}
	resp, _ = doAs(aliceCookie, http.MethodPut, "/v1/governance/tool-policies", map[string]any{
		"allowCustomMcpServers": false,
		"defaultAction":         "allow",
		"rules":                 []map[string]any{{"pattern": "billing:delete_*", "action": "block", "reason": "no deletes"}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice update tool governance: %d", resp.StatusCode)
	}
	_, simA := doAs(aliceCookie, http.MethodPost, "/v1/governance/tool-policies/simulate", map[string]any{"toolName": "billing:delete_invoice"})
	_, simB := doAs(bobCookie, http.MethodPost, "/v1/governance/tool-policies/simulate", map[string]any{"toolName": "billing:delete_invoice"})
	if simA["decision"].(map[string]any)["action"] != "block" {
		t.Fatalf("Org A rule did not apply: %v", simA)
	}
	if simB["decision"].(map[string]any)["action"] != "allow" {
		t.Fatalf("Org A rule leaked into Org B: %v", simB)
	}

	// --- 4. Members & API keys isolation (plus cross-tenant email hijack check) ---
	resp, invited := doAs(aliceCookie, http.MethodPost, "/v1/members", map[string]any{"email": "dev@alpha.test", "role": "developer"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice invite teammate: %d %v", resp.StatusCode, invited)
	}
	invitedID := invited["id"].(string)
	// Bob may invite dev@alpha.test too (that must not block Alice's invitation or
	// reveal it), but what he sees and controls is his own invitation only.
	resp, bobInvite := doAs(bobCookie, http.MethodPost, "/v1/members", map[string]any{"email": "dev@alpha.test", "role": "admin"})
	if resp.StatusCode != http.StatusCreated || bobInvite["id"] == invitedID || bobInvite["tenantId"] != wsB {
		t.Fatalf("bob inviting alice's member: %d %v", resp.StatusCode, bobInvite)
	}
	if resp, _ := doAs(bobCookie, http.MethodDelete, "/v1/members/"+invitedID, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob deleting alice's member: %d, want 404", resp.StatusCode)
	}
	resp, keyResp := doAs(aliceCookie, http.MethodPost, "/v1/api-keys", map[string]any{"name": "ci", "role": "developer"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice create API key: %d %v", resp.StatusCode, keyResp)
	}
	aliceKeySecret := keyResp["secret"].(string)
	aliceKeyID := keyResp["key"].(map[string]any)["id"].(string)
	if resp, _ := doAs(bobCookie, http.MethodDelete, "/v1/api-keys/"+aliceKeyID, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob revoking alice's API key: %d, want 404", resp.StatusCode)
	}
	// Alice's API key creates an agent in Org A; Bob cannot see it.
	resp, agtA := e.do(http.MethodPost, "/v1/agents", aliceKeySecret, agentBody("alpha-bot"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice API key create agent: %d %v", resp.StatusCode, agtA)
	}
	if resp, _ := doAs(bobCookie, http.MethodGet, "/v1/agents/"+agtA["id"].(string), nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob reading alice's agent: %d, want 404", resp.StatusCode)
	}

	// --- 5. Multi-workspace within Organization A ---
	resp, stagingWs := doAs(aliceCookie, http.MethodPost, "/v1/workspaces", map[string]any{"name": "Alpha Staging"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice create 2nd workspace in Org A: %d %v", resp.StatusCode, stagingWs)
	}
	stagingID := stagingWs["id"].(string)
	if stagingWs["orgId"] != orgA || !strings.HasPrefix(stagingID, "ws_") {
		t.Fatalf("expected staging workspace under org %s with generated ws_* id, got %v", orgA, stagingWs)
	}
	_, listWsA := doAs(aliceCookie, http.MethodGet, "/v1/workspaces", nil)
	if !strings.Contains(toJSON(listWsA), wsA) || !strings.Contains(toJSON(listWsA), stagingID) || strings.Contains(toJSON(listWsA), wsB) || strings.Contains(toJSON(listWsA), `"default"`) {
		t.Fatalf("Org A workspace list mismatch: %v", listWsA)
	}
	// Alice can switch to her 2nd workspace, cannot switch to Bob's or default.
	if resp, _ := doAs(aliceCookie, http.MethodGet, "/v1/agents", nil, WorkspaceHeader, stagingID); resp.StatusCode != http.StatusOK {
		t.Fatalf("alice switching to own org staging workspace: %d", resp.StatusCode)
	}
	if resp, _ := doAs(aliceCookie, http.MethodGet, "/v1/agents", nil, WorkspaceHeader, wsB); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("alice switching to Bob's workspace: %d, want 403", resp.StatusCode)
	}
	if resp, _ := doAs(aliceCookie, http.MethodGet, "/v1/agents", nil, WorkspaceHeader, "default"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("alice switching to default workspace: %d, want 403", resp.StatusCode)
	}
	// Alice cannot delete her primary workspace, CAN delete empty secondary workspace.
	if resp, _ := doAs(aliceCookie, http.MethodDelete, "/v1/workspaces/"+wsA, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("alice deleting primary workspace: %d, want 400", resp.StatusCode)
	}
	if resp, _ := doAs(aliceCookie, http.MethodDelete, "/v1/workspaces/"+stagingID, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("alice deleting secondary org workspace: %d, want 200", resp.StatusCode)
	}

	// --- 6. Fleet cluster isolation & Vertex credential protection ---
	resp, clsA := doAs(aliceCookie, http.MethodPost, "/v1/fleet/clusters", map[string]any{
		"name": "Alpha GKE", "target": "gke-gvisor", "mode": "guided", "region": "us-central1",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice deploy guided cluster: %d %v", resp.StatusCode, clsA)
	}
	clsAID := clsA["cluster"].(map[string]any)["id"].(string)
	_, fleetB := doAs(bobCookie, http.MethodGet, "/v1/fleet/clusters", nil)
	if strings.Contains(toJSON(fleetB), clsAID) {
		t.Fatalf("Org B saw Org A's cluster: %v", fleetB)
	}
	if resp, _ := doAs(bobCookie, http.MethodDelete, "/v1/fleet/clusters/"+clsAID, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("Org B deleting Org A's cluster: %d, want 404", resp.StatusCode)
	}
	if resp, _ := doAs(aliceCookie, http.MethodPost, "/v1/fleet/clusters/local/drain", map[string]any{"draining": true}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-operator draining local cluster: %d, want 403", resp.StatusCode)
	}
	// Non-operator cannot deploy Vertex Agent Engine without supplying their own service account JSON.
	resp, vertexErr := doAs(aliceCookie, http.MethodPost, "/v1/fleet/clusters", map[string]any{
		"name": "Sneaky Vertex", "target": "vertex-agent-engine", "mode": "control-plane",
		"projectId": "my-proj", "region": "us-central1", "engine": "123456",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-operator Vertex deploy without credentials: %d %v, want 400", resp.StatusCode, vertexErr)
	}
	resp, vSetup := doAs(aliceCookie, http.MethodGet, "/v1/fleet/vertex-setup", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice GET /v1/fleet/vertex-setup: %d", resp.StatusCode)
	}
	if vSetup["serviceAccount"] != nil && vSetup["serviceAccount"] != "" {
		t.Fatalf("vertex-setup leaked control plane serviceAccount to non-operator: %v", vSetup)
	}

	// --- 7. Memory isolation ---
	_ = e.srv.Store.PutMemory(mcpproxy.MemoryEntry{ID: "m_def", Scope: "user:u1", Key: "k", Value: "operator-secret"})
	_ = e.srv.Store.PutMemory(mcpproxy.MemoryEntry{ID: "m_a", Scope: "tenant:" + wsA + ":user:u1", Key: "k", Value: "alpha-fact"})
	_ = e.srv.Store.PutMemory(mcpproxy.MemoryEntry{ID: "m_b", Scope: "tenant:" + wsB + ":user:u1", Key: "k", Value: "beta-fact"})
	resp, memA := doAs(aliceCookie, http.MethodGet, "/v1/memory?scope=user:u1", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(toJSON(memA), "alpha-fact") || strings.Contains(toJSON(memA), "beta-fact") || strings.Contains(toJSON(memA), "operator-secret") {
		t.Fatalf("Org A memory search leaked or missed: %d %v", resp.StatusCode, memA)
	}
	if resp, _ := doAs(aliceCookie, http.MethodGet, "/v1/memory?scope=tenant:"+wsB+":user:u1", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Org A querying Org B memory scope: %d, want 403", resp.StatusCode)
	}

	// --- 8. Operator-only endpoints stay 403 for non-operator admins ---
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, "/v1/auth/sso", map[string]any{"enabled": false}},
		{http.MethodPost, "/v1/auth/sso/scim-token", nil},
		{http.MethodPost, "/v1/vault/rotate", map[string]any{"keyVersion": "v2"}},
		{http.MethodPost, "/v1/oauth/providers", map[string]any{"name": "gh", "authUrl": "https://a", "tokenUrl": "https://t"}},
		{http.MethodPost, "/v1/channels/slack/config", map[string]any{"defaultAgentId": "agt_1"}},
		{http.MethodPut, "/v1/workspaces/default", map[string]any{"name": "hacked"}},
	} {
		resp, _ := doAs(aliceCookie, c.method, c.path, c.body)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("non-operator admin %s %s: got %d, want 403", c.method, c.path, resp.StatusCode)
		}
	}
}

func TestMultiTenantPersistenceSurvivesRestart(t *testing.T) {
	pst := enterprise.NewMemoryPersistence()
	e1 := newTestEnv(t)
	if err := e1.srv.Governance.UsePersistence(pst); err != nil {
		t.Fatal(err)
	}
	if _, err := e1.srv.Governance.UpdateSSO(enterprise.SSOConfig{
		Enabled: true, Protocol: "oidc", Issuer: "https://idp.test", ClientID: "c", OpenSignup: true,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := e1.srv.Governance.SignInSSOIdentityWithMeta(enterprise.SSOIdentity{
		Issuer: "https://idp.test", Subject: "u1", Email: "founder@startup.io", Name: "Founder",
	})
	if err != nil || !res.SignedUp {
		t.Fatalf("signup failed: res=%+v err=%v", res, err)
	}
	wsID := res.Workspace.ID
	orgID := res.Workspace.OrgID
	if _, err := e1.srv.Governance.UpdateModelProviderForTenant(wsID, "openai", func(c *enterprise.ModelProviderConfig) {
		c.HasAPIKey = true
		c.KeyPrefix = "sk-abc…1234"
		c.DefaultModel = "gpt-6.2-sol"
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e1.srv.Governance.UpdateToolGovernanceForTenant(wsID, enterprise.WorkspaceToolGovernance{
		AllowCustomMCPServers: false,
		DefaultAction:         "approve",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate restart with a fresh server attached to the same persistence store.
	e2 := newTestEnv(t)
	if err := e2.srv.Governance.UsePersistence(pst); err != nil {
		t.Fatal(err)
	}
	if !e2.srv.Governance.SSO().OpenSignup {
		t.Fatal("OpenSignup did not survive restart")
	}
	if org, ok := e2.srv.Governance.OrganizationByID(orgID); !ok || org.ID != orgID {
		t.Fatalf("Organization %s did not survive restart", orgID)
	}
	if ws, ok := e2.srv.Governance.WorkspaceByID(wsID); !ok || ws.OrgID != orgID {
		t.Fatalf("Workspace %s (org=%s) did not survive restart: %+v", wsID, orgID, ws)
	}
	if mp, ok := e2.srv.Governance.GetModelProviderForTenant(wsID, "openai"); !ok || !mp.HasAPIKey || mp.DefaultModel != "gpt-6.2-sol" {
		t.Fatalf("tenant model provider did not survive restart: %+v", mp)
	}
	if defMP, _ := e2.srv.Governance.GetModelProviderForTenant(defaultTenant, "openai"); defMP.HasAPIKey {
		t.Fatalf("tenant model provider bled into default after restart: %+v", defMP)
	}
	if gov := e2.srv.Governance.GetToolGovernanceForTenant(wsID); gov.AllowCustomMCPServers || gov.DefaultAction != "approve" {
		t.Fatalf("tenant tool governance did not survive restart: %+v", gov)
	}
	if defGov := e2.srv.Governance.GetToolGovernanceForTenant(defaultTenant); !defGov.AllowCustomMCPServers {
		t.Fatalf("tenant tool governance bled into default after restart: %+v", defGov)
	}
}

func TestSSOPublicNamesGoogle(t *testing.T) {
	for _, c := range []struct{ protocol, issuer, displayName, want string }{
		{"oidc", "https://accounts.google.com", "", "Google"},
		{"oidc", "https://accounts.google.com/", "", "Google"},
		{"oidc", "https://accounts.google.com", "Acme", "Acme"},
		{"oidc", "https://idp.example.com", "", ""},
		{"oidc", "https://accounts.google.com.example.com", "", ""},
		{"saml", "https://accounts.google.com", "", ""},
	} {
		gov := enterprise.NewGovernance()
		if _, err := gov.UpdateSSO(enterprise.SSOConfig{Protocol: c.protocol, Issuer: c.issuer, DisplayName: c.displayName, ClientID: "id", ClientSecret: "secret"}); err != nil {
			t.Fatal(err)
		}
		if got := (&Server{Governance: gov}).ssoPublic()["displayName"]; got != c.want {
			t.Errorf("%s issuer %s, name %q: got %q, want %q", c.protocol, c.issuer, c.displayName, got, c.want)
		}
	}
}
